import { Card } from "primereact/card";
import { Avatar } from "primereact/avatar";
import { Post } from "./gallery";

export default function MediaCard({
    post,
    customClass,
    click,
    index,
}: {
    post: Post;
    customClass?: string;
    index: number;
    click: (index: number) => void;
}) {
    const header = (
        <div className="flex flex-nowrap gap-1 justify-between">
            <a
                href={post.subreddit_href}
                target="_blank"
                rel="noopener noreferrer"
                className="flex-1 truncate p-4"
            >
                {post.subreddit}
            </a>
            <a
                href={post.author_href}
                target="_blank"
                rel="noopener noreferrer"
                className="flex flex-1 truncate p-4 justify-end"
            >
                {post.author}
            </a>
        </div>
    );

    const media = post.media?.[0];
    const poster = media?.poster || "";

    return (
        <div className="card flex truncate justify-content-center">
            <Card
                title={post.title}
                subTitle={
                    post.media && post.media.length > 1 ? (
                        <Avatar
                            image="/image-gallery-svgrepo-com.svg"
                            className="text-white"
                            style={{
                                backgroundColor: "var(--primary-100)",
                            }}
                        />
                    ) : null
                }
                header={header}
                className={` w-full ${customClass}`}
                pt={{
                    // root: { className: "w-full" },
                    title: {
                        className: "text-wrap font-normal leading-none text-lg",
                    },
                    body: {
                        className: "pt-0 cursor-pointer",
                        onClick: () => {
                            click(index);
                        },
                    },
                }}
            >
                {media &&
                    (media.kind === "image" ? (
                        <img
                            alt="Card"
                            src={media.srcs ? media.srcs[0] : ""}
                            className="object-contain w-[100%] h-[300px] "
                            loading="lazy"
                            decoding="async"
                        />
                    ) : (
                        <div className="relative h-[300px] w-full overflow-hidden bg-black">
                            {poster ? (
                                <img
                                    alt=""
                                    src={poster}
                                    className="h-full w-full object-contain"
                                    loading="lazy"
                                    decoding="async"
                                />
                            ) : (
                                <div className="flex h-full w-full items-center justify-center text-sm text-white/70">
                                    Video
                                </div>
                            )}
                            <div className="pointer-events-none absolute inset-0 flex items-center justify-center bg-gradient-to-t from-black/30 via-transparent to-transparent">
                                <div className="flex h-14 w-14 items-center justify-center rounded-full bg-black/60 shadow-lg ring-1 ring-white/20 backdrop-blur-sm">
                                    <i
                                        className="pi pi-play-circle text-3xl text-white"
                                        aria-hidden="true"
                                    />
                                </div>
                            </div>
                        </div>
                    ))}
            </Card>
        </div>
    );
}
