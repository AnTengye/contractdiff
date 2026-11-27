import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { contractActions, contractStore, diffStore, diffActions } from '@/store';
import { handleFileUpload } from '@/features/upload/handlers';
import { uploadContract, pollForResult, type PollResult } from '@/services/api';
import { computeTextDiffV2 } from '@/services/diff/textv2';
import { runComparisonV3, cancelComparison } from './comparisonV3';
import { aiDiffAPI, AIContractUnavailableError, type AIJob } from '@/services/api/aiDiff';

vi.mock('@/services/api/aiDiff', async importOriginal => ({
  ...await importOriginal<typeof import('@/services/api/aiDiff')>(),
  aiDiffAPI: { create: vi.fn(), get: vi.fn() },
}));
vi.mock('@/services/api', () => ({ uploadContract: vi.fn(), pollForResult: vi.fn(), invalidateCache: vi.fn() }));
class WorkerStub {
  static instance: WorkerStub;
  onmessage: ((e:{data:unknown})=>void)|null=null;
  onerror: (()=>void)|null=null;
  constructor(){WorkerStub.instance=this;}
  postMessage():void {}
  terminate():void {}
}
const data={paragraphs:[{text:'金额100.00元',page:1}]};
let finishAI: (job:AIJob)=>void;
beforeEach(()=>{
  vi.stubGlobal('Worker',WorkerStub);vi.stubGlobal('document',{getElementById:()=>null});
  vi.stubGlobal('localStorage', { getItem: () => 'test-session' });
  contractActions.setData('left',data,'L','/l.pdf','pdf','l.pdf');
  contractActions.setData('right',data,'R','/r.pdf','pdf','r.pdf');
  vi.mocked(aiDiffAPI.create).mockImplementation(()=>new Promise(resolve=>{finishAI=resolve;}));
});
afterEach(()=>{cancelComparison();contractActions.reset();diffActions.reset();vi.unstubAllGlobals();vi.clearAllMocks();});
function completed(): AIJob {return {id:'job',status:'completed',phase:'done',model:'gpt-6-luna',reasoning:'medium',documents:{left:{pdf_hash:'',result_signature:'',units:[]},right:{pdf_hash:'',result_signature:'',units:[]}},findings:[],format_status:'unavailable',warnings:[]};}
describe('algorithm-first asynchronous AI lifecycle',()=>{
  it('returns the algorithm immediately while AI is pending, then publishes AI',async()=>{
    const pending=runComparisonV3(),result=computeTextDiffV2(data,data);
    WorkerStub.instance.onmessage!({data:{result}});
    expect(await pending).toBe(result);
    expect(diffStore.getState().textDiffResult).toBe(result);
    expect(diffStore.getState().aiStatus).toBe('running');
    expect(diffStore.getState().isComparing).toBe(false);
    const request=vi.mocked(aiDiffAPI.create).mock.calls[0]![0];
    expect(request.options.ignore_punctuation).toBe(false);
    finishAI(completed());
    await vi.waitFor(()=>expect(diffStore.getState().aiStatus).toBe('completed'));
  });
  it('keeps algorithm output on API failure',async()=>{
    vi.mocked(aiDiffAPI.create).mockRejectedValueOnce(new Error('HTTP 503'));
    const pending=runComparisonV3(),result=computeTextDiffV2(data,data);
    WorkerStub.instance.onmessage!({data:{result}});await pending;
    await vi.waitFor(()=>expect(diffStore.getState().aiStatus).toBe('failed'));
    expect(diffStore.getState().textDiffResult).toBe(result);
    expect(diffStore.getState().comparisonId).toBeTruthy();
    expect(diffStore.getState().error).toBeNull();
  });
  it('restores the unavailable side and reruns AI with the new document ID', async () => {
    const source = { name: 'right.pdf' } as File;
    const previous = { paragraphs: [{ text: '金额120.00元', page: 1 }] };
    const restored = { paragraphs: [{ text: '金额120元', page: 1 }] };
    vi.mocked(uploadContract)
      .mockResolvedValueOnce({ id: 'before-restart' })
      .mockResolvedValueOnce({ id: 'after-restart' });
    vi.mocked(pollForResult).mockResolvedValueOnce({ data: previous, pdfUrl: '/old.pdf' });
    await handleFileUpload(source, 'right');

    let finishRestore!: (result: PollResult) => void;
    vi.mocked(pollForResult).mockImplementationOnce(() => new Promise(resolve => { finishRestore = resolve; }));
    vi.mocked(aiDiffAPI.create)
      .mockRejectedValueOnce(new AIContractUnavailableError('文档已失效', ['right']))
      .mockResolvedValueOnce(completed());

    const firstRun = runComparisonV3();
    const firstWorker = WorkerStub.instance;
    const initialResult = computeTextDiffV2(data, previous);
    firstWorker.onmessage!({ data: { result: initialResult } });
    await firstRun;
    await vi.waitFor(() => expect(pollForResult).toHaveBeenCalledTimes(2));
    expect(diffStore.getState().aiStatus).toBe('restoringDocuments');
    expect(diffStore.getState().textDiffResult).toBe(initialResult);
    expect(uploadContract).toHaveBeenLastCalledWith(source, undefined, false, expect.objectContaining({ sessionToken: 'test-session' }));

    finishRestore({ data: restored, pdfUrl: '/new.pdf' });
    await vi.waitFor(() => expect(WorkerStub.instance).not.toBe(firstWorker));
    const newResult = computeTextDiffV2(data, restored);
    WorkerStub.instance.onmessage!({ data: { result: newResult } });
    await vi.waitFor(() => expect(diffStore.getState().aiStatus).toBe('completed'));
    expect(contractStore.getState().right.pdfUrl).toBe('/new.pdf');
    expect(diffStore.getState().textDiffResult).toBe(newResult);
    expect(aiDiffAPI.create).toHaveBeenCalledTimes(2);
    expect(aiDiffAPI.create).toHaveBeenLastCalledWith(expect.objectContaining({ left_id: 'L', right_id: 'after-restart' }), expect.any(AbortSignal));
  });
  it('prompts for the original files when they are unavailable in the tab', async () => {
    vi.mocked(aiDiffAPI.create).mockRejectedValueOnce(new AIContractUnavailableError('请重新上传原件和修改件', ['left', 'right']));
    const pending = runComparisonV3();
    const result = computeTextDiffV2(data, data);
    WorkerStub.instance.onmessage!({ data: { result } });
    await pending;
    await vi.waitFor(() => expect(diffStore.getState().aiStatus).toBe('documentsUnavailable'));
    expect(diffStore.getState().aiError).toBe('请重新上传原件和修改件');
    expect(diffStore.getState().textDiffResult).toBe(result);
    expect(uploadContract).not.toHaveBeenCalled();
  });
  it('rejects late AI after switching documents',async()=>{
    const pending=runComparisonV3(),result=computeTextDiffV2(data,data);
    WorkerStub.instance.onmessage!({data:{result}});await pending;
    contractActions.resetSide('left');finishAI(completed());
    await Promise.resolve();await Promise.resolve();
    expect(diffStore.getState().textDiffResult).toBeNull();
    expect(diffStore.getState().aiJob).toBeNull();
    expect(diffStore.getState().aiStatus).toBe('idle');
  });
});
